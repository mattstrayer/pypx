package wheel

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"strings"
)

// A wheel read by range requests fetches what it will read before it reads it. The
// central directory says where every entry sits, so the sources can be fetched as a
// few large ranges, in parallel, without the bytes of the binaries between them.
// Reading entries one by one and guessing ahead fetched most of a wheel whose
// sources sit between binaries, one request at a time.

const (
	// planMaxGap is the most unwanted bytes one request still spans to join two
	// wanted entries. Joining costs more bytes; separate requests cost a round trip
	// each. scipy's sources need 43 requests and 5.0 MiB at a gap of 64 KiB, and 17
	// requests and 8.0 MiB at 256 KiB.
	planMaxGap = 256 * 1024
	// planGapBudget bounds all the unwanted bytes a plan spans, as a share of the
	// wanted bytes plus planGapFloor, so a wheel that spaces tiny sources one
	// planMaxGap apart cannot turn into a whole download.
	planGapBudget = 2 // one unwanted byte for every planGapBudget wanted bytes
	planGapFloor  = 4 * 1024 * 1024
	// planMaxRequest is the largest range one request asks for. A longer span is
	// split, so its parts transfer in parallel.
	planMaxRequest = 4 * 1024 * 1024
	// planParallel is the number of requests in flight for one wheel. They share
	// one HTTP/2 connection to the file host.
	planParallel = 4
)

// span is the byte range [start, end) of an archive.
type span struct{ start, end int64 }

func (s span) len() int64 { return s.end - s.start }

// errNoPlan means the archive's directory cannot be read for a plan. Reading it
// without one is still correct.
var errNoPlan = errors.New("wheel: no read plan")

const (
	eocdMaxComment   = 1<<16 - 1
	centralSignature = 0x02014b50
	centralLen       = 46
)

// readCentralDirectory returns the offset of each entry's local header, and of the
// directory itself where the last entry ends. archive/zip reads the same directory
// but keeps no offsets, and files are the entries it read: a directory that does
// not list them, name for name, is not planned. An archive that uses zip64 holds
// marker values in the fields read here, which fail those checks, so it is not
// planned either; archive/zip still reads it.
//
// The directory is read record by record, so a false size in the end record
// allocates nothing.
func readCentralDirectory(ra io.ReaderAt, size int64, files []*zip.File) (offsets []int64, dirStart int64, err error) {
	tailLen := min(size, eocdLen+eocdMaxComment)
	tail := make([]byte, tailLen)
	if _, err := ra.ReadAt(tail, size-tailLen); err != nil && err != io.EOF {
		return nil, 0, err
	}
	end := bytes.LastIndex(tail, []byte{'P', 'K', 5, 6})
	if end < 0 || len(tail)-end < eocdLen {
		return nil, 0, errNoPlan
	}
	eocd := tail[end:]
	count := int(binary.LittleEndian.Uint16(eocd[10:]))
	dirSize := int64(binary.LittleEndian.Uint32(eocd[12:]))
	dirOffset := int64(binary.LittleEndian.Uint32(eocd[16:]))
	// archive/zip allows bytes before the archive, as a self-extracting archive has.
	base := (size - tailLen + int64(end)) - dirSize - dirOffset
	dirStart = base + dirOffset
	if count != len(files) || base < 0 || dirStart+dirSize > size {
		return nil, 0, errNoPlan
	}

	dir := bufio.NewReader(io.NewSectionReader(ra, dirStart, dirSize))
	var record [centralLen]byte
	var name []byte
	offsets = make([]int64, 0, count)
	for _, f := range files {
		if _, err := io.ReadFull(dir, record[:]); err != nil {
			return nil, 0, errNoPlan
		}
		if binary.LittleEndian.Uint32(record[:]) != centralSignature {
			return nil, 0, errNoPlan
		}
		nameLen := int(binary.LittleEndian.Uint16(record[28:]))
		skip := int(binary.LittleEndian.Uint16(record[30:])) + int(binary.LittleEndian.Uint16(record[32:]))
		offset := binary.LittleEndian.Uint32(record[42:])
		name = slices.Grow(name[:0], nameLen)[:nameLen]
		if _, err := io.ReadFull(dir, name); err != nil || string(name) != f.Name {
			return nil, 0, errNoPlan
		}
		if _, err := dir.Discard(skip); err != nil {
			return nil, 0, errNoPlan
		}
		offsets = append(offsets, base+int64(offset))
	}
	return offsets, dirStart, nil
}

// rangePlan is what to fetch to read the wanted entries of one archive.
type rangePlan struct {
	// spans are sorted, do not overlap, and are each at most planMaxRequest long.
	spans []span
	// bytes is the total length of spans.
	bytes int64
	// starts[i] is where entry i of the archive's directory begins, or -1 if the
	// plan does not read it. They rise with i when the archive stores entries in
	// directory order, which lets a reader release what it has passed.
	starts    []int64
	monotonic bool
}

// entryWanted reports whether extractPyFiles reads the entry: a source file that is
// not test code, or the wheel's own top_level.txt. A wheel has one, and extractPyFiles
// reads only the first that reads, so isFirstTopLevel says whether this is it.
func entryWanted(name string, testDirs map[string]bool, isFirstTopLevel bool) bool {
	switch {
	case strings.Contains(name, "__pycache__"):
		return false
	case isTopLevelTxt(name):
		return isFirstTopLevel
	}
	return isSourceEntry(name) && !IsTestModule(SourcePath(name), testDirs)
}

// isTopLevelTxt reports whether name is the wheel's own {name}.dist-info/top_level.txt.
// Vendored distributions (pkg/_vendor/x.dist-info/...) do not count.
func isTopLevelTxt(name string) bool {
	return strings.HasSuffix(name, ".dist-info/top_level.txt") && strings.Count(name, "/") == 1
}

// planRanges plans the reads of the entries of r that entryWanted accepts. heldFrom
// is the offset from which the reader already holds the archive's bytes, which is
// its prefetched tail. It returns errNoPlan if the directory is unreadable, and
// ErrTooLarge if the wanted entries alone exceed MaxDecompressedTotal: an entry's
// inflated size is at least about its compressed size, so no extraction could read
// them.
func planRanges(ra io.ReaderAt, size, heldFrom int64, r *zip.Reader) (*rangePlan, error) {
	offsets, dirStart, err := readCentralDirectory(ra, size, r.File)
	if err != nil {
		return nil, err
	}

	// An entry's region runs from its header to the next entry's header, or to the
	// directory. That holds its data and any data descriptor, with no guess about
	// the local header's extra field.
	order := make([]int, len(offsets))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return int(offsets[a] - offsets[b]) })

	testDirs := TestDirs(sourceEntryNames(r.File))
	firstTopLevel := slices.IndexFunc(r.File, func(f *zip.File) bool {
		return !strings.Contains(f.Name, "__pycache__") && isTopLevelTxt(f.Name)
	})
	plan := &rangePlan{starts: make([]int64, len(offsets)), monotonic: true}
	var regions []span
	var wanted int64
	for k, i := range order {
		plan.starts[i] = -1
		if !entryWanted(r.File[i].Name, testDirs, i == firstTopLevel) {
			continue
		}
		next := dirStart
		for _, j := range order[k+1:] {
			if offsets[j] > offsets[i] {
				next = offsets[j]
				break
			}
		}
		region := span{offsets[i], min(next, dirStart)}
		if region.len() <= 0 {
			return nil, errNoPlan
		}
		plan.starts[i] = region.start
		wanted += region.len()
		if wanted > MaxDecompressedTotal {
			return nil, ErrTooLarge
		}
		regions = append(regions, region)
	}
	last := int64(-1)
	for _, s := range plan.starts {
		if s < 0 {
			continue
		}
		if s < last {
			plan.monotonic = false
		}
		last = s
	}

	plan.spans = mergeRegions(regions, wanted/planGapBudget+planGapFloor, heldFrom)
	for _, s := range plan.spans {
		plan.bytes += s.len()
	}
	return plan, nil
}

// mergeRegions joins regions, which are sorted by start, whose gaps are at most
// planMaxGap while the unwanted bytes joined stay within gapBudget. It then drops
// the bytes at heldFrom and after, and splits spans longer than planMaxRequest.
func mergeRegions(regions []span, gapBudget, heldFrom int64) []span {
	var merged []span
	for _, region := range regions {
		if n := len(merged); n > 0 {
			gap := region.start - merged[n-1].end
			if gap <= planMaxGap && gap <= gapBudget {
				gapBudget -= max(gap, 0)
				merged[n-1].end = max(merged[n-1].end, region.end)
				continue
			}
		}
		merged = append(merged, region)
	}

	var spans []span
	for _, s := range merged {
		s.end = min(s.end, heldFrom)
		for s.len() > 0 {
			part := span{s.start, min(s.end, s.start+planMaxRequest)}
			spans = append(spans, part)
			s.start = part.end
		}
	}
	return spans
}
